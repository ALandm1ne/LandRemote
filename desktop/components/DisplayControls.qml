pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Layouts

// One display request per edit. A resolution and its rate must describe
// the same advertised mode, even if the host changes its list mid-edit.
KleinGroup {
    id: controls
    required property var displayState
    readonly property var mode: displayState.currentMode || ({})
    readonly property var dpi: displayState.dpi || ({})
    readonly property var resolutions: displayState.resolutions || []
    readonly property var scales: dpi.supported ? dpi.availablePercents || [] : []
    readonly property bool popupOpen: resolutionBox.popup.visible || rateBox.popup.visible || dpiBox.popup.visible
    readonly property string currentSize: size(mode.width, mode.height)
    readonly property int currentRate: mode.refreshHz || 0
    readonly property int currentScale: dpi.currentPercent || 0
    property string draftSize: ""
    property int draftRate: -1
    property int draftScale: -1
    readonly property var selection: resolutionFor(draftSize || currentSize)
    readonly property var rates: ratesFor(selection)
    readonly property bool newSize: !!draftSize && draftSize !== currentSize
    readonly property int selectedRate: draftRate >= 0 ? draftRate
        : newSize && !rates.includes(currentRate) ? rates[0] ?? 0 : currentRate
    readonly property bool modeEdited: newSize || selectedRate !== currentRate
    readonly property bool scaleEdited: draftScale >= 0 && draftScale !== currentScale
    signal applied(var change)
    variant: "plain"
    verticalPadding: Theme.spaceSM
    rowSpacing: Theme.spaceSM

    function size(w, h) { return w && h ? w + " × " + h : "" }
    function resolutionFor(value) { return resolutions.find(r => size(r.Width, r.Height) === value) }
    function ratesFor(entry) { return !entry ? [] : entry.RefreshRatesHz?.length ? entry.RefreshRatesHz : [0] }
    function rate(hz) { return hz > 0 ? hz + " Hz" : qsTr("默认") }
    function mark(label, current, recommended = false) {
        return label + (current ? qsTr(" · 当前") : "") + (recommended ? qsTr(" · 推荐") : "")
    }
    function reset() {
        draftSize = ""
        draftRate = -1
        draftScale = -1
    }
    onVisibleChanged: reset()
    // A topology refresh can remove one pending choice while the others
    // remain valid. A refresh rate always belongs to its chosen resolution.
    onResolutionsChanged: {
        const target = resolutionFor(draftSize || currentSize)
        if (!target) {
            draftSize = ""
            draftRate = -1
        } else if (draftRate >= 0 && !ratesFor(target).includes(draftRate)) {
            draftRate = -1
        }
    }
    onScalesChanged: if (!scales.includes(draftScale)) draftScale = -1
    onCurrentSizeChanged: {
        if (!draftSize) draftRate = -1
        if (draftSize === currentSize) draftSize = ""
    }
    onCurrentRateChanged: if (!draftSize && draftRate === currentRate) draftRate = -1
    onCurrentScaleChanged: if (draftScale === currentScale) draftScale = -1

    component Setting: RowLayout {
        required property string label
        Layout.fillWidth: true
        spacing: Theme.spaceSM
        PlainLabel {
            Layout.preferredWidth: 72
            text: parent.label
            font.pixelSize: Theme.compact
        }
    }
    Setting {
        label: qsTr("分辨率")
        KleinComboBox {
            id: resolutionBox
            objectName: "displayResolution"
            Accessible.name: qsTr("远程分辨率")
            Layout.fillWidth: true
            enabled: count > 0
            model: controls.resolutions.map(r => {
                const value = controls.size(r.Width, r.Height)
                return {label: controls.mark(value, value === controls.currentSize), value}
            })
            currentIndex: model.findIndex(entry => entry.value === (controls.draftSize || controls.currentSize))
            displayText: currentText || (controls.currentSize ? controls.mark(controls.currentSize, true) : "")
            placeholderText: count ? qsTr("选择分辨率") : qsTr("暂无可选分辨率")
            onActivated: index => {
                controls.draftSize = model[index].value === controls.currentSize ? "" : model[index].value
                controls.draftRate = -1
            }
        }
    }
    Setting {
        label: qsTr("刷新率")
        KleinComboBox {
            id: rateBox
            objectName: "displayRefresh"
            Accessible.name: qsTr("远程刷新率")
            Layout.fillWidth: true
            enabled: count > 0
            model: controls.rates.map(hz => ({
                label: controls.mark(controls.rate(hz), !controls.newSize && hz === controls.currentRate),
                value: hz
            }))
            currentIndex: model.findIndex(entry => entry.value === controls.selectedRate)
            displayText: currentText || (!controls.newSize && controls.currentRate
                ? controls.mark(controls.rate(controls.currentRate), true) : "")
            placeholderText: qsTr("选择分辨率后可用")
            onActivated: index => {
                const value = model[index].value
                controls.draftRate = !controls.newSize && value === controls.currentRate ? -1 : value
            }
        }
    }
    Setting {
        label: qsTr("系统缩放")
        KleinComboBox {
            id: dpiBox
            objectName: "displayDpi"
            Accessible.name: qsTr("Windows DPI 缩放")
            Layout.fillWidth: true
            enabled: count > 0
            model: controls.scales.map(percent => ({
                label: controls.mark(percent + "%", percent === controls.currentScale,
                                     percent === controls.dpi.recommendedPercent),
                value: percent
            }))
            currentIndex: model.findIndex(entry => entry.value === (controls.draftScale >= 0
                ? controls.draftScale : controls.currentScale))
            displayText: currentText || (controls.currentScale ? controls.mark(controls.currentScale + "%", true) : "")
            placeholderText: controls.dpi.supported ? qsTr("暂无可选比例") : qsTr("被控端不支持更改")
            onActivated: index => controls.draftScale = model[index].value === controls.currentScale ? -1 : model[index].value
        }
    }
    RowLayout {
        Layout.fillWidth: true
        PlainLabel {
            Layout.fillWidth: true
            textRole: "caption"
            color: Theme.secondary
            wrapMode: Text.Wrap
            text: !controls.dpi.supported ? qsTr("被控端不支持更改缩放")
                : controls.dpi.recommendedPercent ? qsTr("推荐缩放 %1%").arg(controls.dpi.recommendedPercent) : ""
        }
        ViewButton {
            objectName: "applyDisplayButton"
            text: qsTr("应用显示设置")
            role: "primary"
            enabled: (controls.modeEdited || controls.scaleEdited)
                && (!controls.modeEdited || (!!controls.selection && controls.rates.includes(controls.selectedRate)))
                && (!controls.scaleEdited || controls.scales.includes(controls.draftScale))
            onClicked: {
                const change = {}
                if (controls.modeEdited) {
                    change.resolutionMode = "custom"
                    change.customWidth = controls.selection.Width
                    change.customHeight = controls.selection.Height
                    change.refreshHz = controls.selectedRate
                }
                if (controls.scaleEdited) {
                    change.dpiMode = "custom"
                    change.customDpiPercent = controls.draftScale
                }
                controls.applied(change)
                controls.reset()
            }
        }
    }
}
