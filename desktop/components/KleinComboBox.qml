pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import "../qt/ui" as Icons

// Callers own the selected value. Each choice supplies a plain-text label.
ComboBox {
    id: picker
    property string placeholderText: ""
    property string optionPrefix: ""
    signal opening()
    signal closed()
    textRole: "label"
    hoverEnabled: true
    implicitHeight: Theme.controlHeight
    implicitWidth: 180
    leftPadding: 10
    rightPadding: 30
    onVisibleChanged: if (!visible) popup.close()

    KleinToolTip {
        objectName: "comboValueToolTip"
        text: picker.displayText
        visible: picker.hovered && picker.contentItem.truncated && !picker.popup.visible && !!text
    }
    contentItem: PlainLabel {
        text: picker.displayText || picker.placeholderText
        verticalAlignment: Text.AlignVCenter
        font.pixelSize: Theme.compact
        color: !picker.enabled ? Theme.muted : picker.displayText ? Theme.ink : Theme.placeholderInk
    }
    indicator: Icons.UtilityIcon {
        x: picker.width - width - Theme.spaceSM
        anchors.verticalCenter: parent.verticalCenter
        width: 16; height: 16
        glyph: "chevronDown"
        ink: picker.enabled ? Theme.secondary : Theme.muted
    }
    background: Rectangle {
        radius: Theme.radius
        border.color: picker.down ? Theme.accent : Theme.lineStrong
        color: !picker.enabled ? Theme.inset : picker.down ? Theme.pressedSurface
            : picker.hovered ? Theme.hoverSurface : Theme.controlSurface
        KleinFocusRing { focused: picker.visualFocus }
    }
    delegate: ItemDelegate {
        id: option
        required property int index
        required property var modelData
        objectName: picker.optionPrefix ? picker.optionPrefix + index : ""
        width: picker.popup.availableWidth
        height: Theme.controlHeight
        enabled: modelData.enabled !== false && !modelData.missing
        highlighted: picker.highlightedIndex === index
        text: modelData.label
        hoverEnabled: true
        KleinToolTip {
            text: option.text
            visible: picker.popup.visible && option.hovered && option.contentItem.truncated
        }
        contentItem: PlainLabel {
            text: option.text
            verticalAlignment: Text.AlignVCenter
            font.pixelSize: Theme.compact
            color: !option.enabled ? Theme.muted : option.modelData.error ? Theme.danger
                : option.index === picker.currentIndex ? Theme.accentText : Theme.ink
        }
        background: Rectangle {
            radius: Theme.smallRadius
            color: option.down ? Theme.pressedSurface : option.highlighted ? Theme.rowSelected
                : option.hovered ? Theme.hoverSurface : Theme.surface
        }
    }
    popup: Popup {
        onAboutToShow: picker.opening()
        onClosed: picker.closed()
        y: picker.height + 3
        width: picker.width
        implicitHeight: Math.min(6 * Theme.controlHeight, list.contentHeight) + 2 * padding
        margins: Theme.spaceSM
        padding: 3
        modal: true; dim: false
        closePolicy: Popup.CloseOnEscape | Popup.CloseOnPressOutsideParent
        contentItem: ListView {
            id: list
            clip: true
            model: picker.popup.visible ? picker.delegateModel : null
            currentIndex: picker.highlightedIndex
            highlightMoveDuration: 0
            ScrollIndicator.vertical: ScrollIndicator {}
        }
        background: KleinSurface { radius: Theme.cardRadius }
    }
}
