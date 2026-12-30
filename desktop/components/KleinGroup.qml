import QtQuick
import QtQuick.Layouts

ColumnLayout {
    id: group
    property string title: ""
    property string caption: ""
    property bool flat: false
    property string variant: "grouped"
    property int padding: 14
    property int verticalPadding: Theme.spaceXS
    property alias rowSpacing: body.spacing
    default property alias content: body.data
    spacing: 6
    Layout.fillWidth: true
    PlainLabel {
        Layout.fillWidth: true
        Layout.leftMargin: 3
        visible: !!text
        text: group.title
        font.pixelSize: Theme.compact
        font.weight: Font.DemiBold
        color: Theme.secondary
    }
    Rectangle {
        Layout.fillWidth: true
        implicitWidth: body.implicitWidth + group.padding * 2
        implicitHeight: body.implicitHeight + group.verticalPadding * 2
        radius: Theme.cardRadius
        color: group.variant === "transparent" ? "transparent" : Theme.groupSurface
        border.width: group.variant === "grouped" && !group.flat ? 1 : 0
        border.color: Theme.line
        ColumnLayout {
            id: body
            anchors.fill: parent
            anchors.leftMargin: group.padding
            anchors.rightMargin: group.padding
            anchors.topMargin: group.verticalPadding
            anchors.bottomMargin: group.verticalPadding
            spacing: 0
        }
    }
    PlainLabel {
        Layout.fillWidth: true
        Layout.leftMargin: 3
        visible: !!text
        text: group.caption
        font.pixelSize: Theme.caption
        color: Theme.secondary
        wrapMode: Text.Wrap
    }
}
