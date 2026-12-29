import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../qt/ui" as Icons

AbstractButton {
    id: control
    property alias expanded: control.checked
    property string detail: ""
    property alias detailObjectName: detailLabel.objectName
    checkable: true
    hoverEnabled: true
    Accessible.name: text
    Accessible.description: (expanded ? qsTr("已展开") : qsTr("已折叠")) + (detail ? " · " + detail : "")
    Layout.fillWidth: true
    implicitHeight: Theme.rowHeight
    implicitWidth: implicitContentWidth + 2 * horizontalPadding
    horizontalPadding: Theme.spaceSM
    contentItem: RowLayout {
        spacing: Theme.spaceSM
        Icons.UtilityIcon {
            implicitWidth: 16; implicitHeight: 16
            glyph: control.expanded ? "chevronDown" : "chevronRight"
            ink: control.enabled ? Theme.secondary : Theme.muted
        }
        PlainLabel {
            text: control.text
            color: control.enabled ? Theme.ink : Theme.muted
            font.weight: Font.Medium
        }
        PlainLabel {
            id: detailLabel
            Layout.fillWidth: true; Layout.minimumWidth: 0
            text: control.detail
            textRole: "caption"
            color: Theme.secondary
            horizontalAlignment: Text.AlignRight
        }
    }
    background: Rectangle {
        radius: Theme.radius
        color: control.down ? Theme.pressedSurface : control.hovered ? Theme.hoverSurface : "transparent"
        KleinFocusRing { focused: control.visualFocus }
    }
}
