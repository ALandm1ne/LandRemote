pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic

Rectangle {
    id: track
    required property var model
    required property var currentValue
    property bool compactLabels: false
    Accessible.role: Accessible.Grouping
    Accessible.name: model.map(choice => choice.label).join(" / ")
    signal chosen(var value)
    readonly property int currentIndex: model.findIndex(choice => choice.value === currentValue)
    property real firstCellMinimumWidth: 0
    readonly property real span: Math.max(0, width - 4)
    readonly property real firstCell: Math.min(span, Math.max(firstCellMinimumWidth, span / Math.max(1, model.length)))
    function boundary(index) {
        if (index <= 0) return 2
        return 2 + Math.round(firstCell + (index - 1) * (span - firstCell) / Math.max(1, model.length - 1))
    }
    function moveSelection(index, step) {
        for (let next = index + step; next >= 0 && next < options.count; next += step) {
            const option = options.objectAt(next)
            if (!option || !option.enabled) continue
            option.forceActiveFocus(Qt.TabFocusReason)
            chosen(option.modelData.value)
            return
        }
    }
    implicitHeight: Theme.controlHeight
    implicitWidth: 84 * model.length + 4
    radius: Theme.radius
    color: Theme.segmentedTrack
    border.color: Theme.line

    Rectangle {
        id: thumb
        visible: track.currentIndex >= 0
        x: track.boundary(track.currentIndex)
        y: 2
        width: track.boundary(track.currentIndex + 1) - track.boundary(track.currentIndex)
        height: parent.height - 4
        radius: Theme.smallRadius
        color: Theme.segmentedThumb
        border.color: Theme.segmentedThumbBorder
        Rectangle {
            visible: Theme.darkMode
            x: thumb.radius; y: 1
            width: Math.max(0, thumb.width - 2 * x); height: 1
            color: Theme.topHighlight
        }
        Behavior on x { NumberAnimation { duration: 120; easing.type: Easing.OutCubic } }
        Behavior on width { NumberAnimation { duration: 120; easing.type: Easing.OutCubic } }
    }
    Instantiator {
        id: options
        model: track.model
        // The old delegate survives until deleteLater. Detach it immediately
        // when a monitor change rebuilds the available frame rates.
        onObjectRemoved: (index, object) => { if (object) object.parent = null }
        delegate: Button {
            id: option
            parent: track
            required property int index
            required property var modelData
            readonly property bool selected: track.currentIndex === index
            objectName: modelData.objectName || ""
            enabled: modelData.enabled !== false
            highlighted: selected
            Accessible.role: Accessible.RadioButton
            Accessible.name: modelData.label
            Accessible.checkable: true
            Accessible.checked: selected
            Keys.onLeftPressed: track.moveSelection(index, -1)
            Keys.onRightPressed: track.moveSelection(index, 1)
            x: track.boundary(index)
            y: 2
            width: track.boundary(index + 1) - x
            height: track.height - 4
            padding: 0
            hoverEnabled: true
            text: modelData.label
            TextMetrics { id: metrics; text: option.modelData.label; font: option.font }
            font.family: Theme.fontFamily
            font.pixelSize: Theme.compact
            font.weight: selected ? Font.DemiBold : Font.Normal
            ToolTip.text: modelData.tooltip || modelData.label
            ToolTip.visible: hovered && (!!modelData.tooltip || contentItem.text !== text)
            ToolTip.delay: 500
            onClicked: track.chosen(modelData.value)
            contentItem: PlainLabel {
                text: option.modelData.shortLabel && (track.compactLabels || option.width < metrics.advanceWidth + 10)
                      ? option.modelData.shortLabel : option.text
                font: option.font
                color: !option.enabled ? Theme.muted
                    : option.selected ? Theme.accentText
                    : Theme.darkMode && !option.down ? Theme.secondary : Theme.selectedSecondary
                horizontalAlignment: Text.AlignHCenter
                verticalAlignment: Text.AlignVCenter
            }
            background: Rectangle {
                radius: Theme.smallRadius
                color: option.down ? Theme.pressedSurface
                     : option.hovered && !option.selected ? Theme.hoverSurface : "transparent"
                KleinFocusRing { focused: option.visualFocus; cornerRadius: Theme.smallRadius }
            }
        }
    }
}
