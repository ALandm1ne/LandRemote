import QtQuick

Rectangle {
    id: badge
    property alias text: label.text
    property string tone: "neutral"
    property string mode: "dot"
    property bool pill: mode === "pill"
    property bool selected: false
    readonly property int inset: pill ? 8 : 0
    readonly property color dotColor: tone === "online" ? Theme.online : tone === "warning" ? Theme.warning
        : tone === "danger" ? Theme.danger : tone === "brand" ? Theme.accent : Theme.muted
    implicitWidth: label.implicitWidth + 12 + 2 * inset
    implicitHeight: pill ? 22 : 18
    radius: pill ? height / 2 : 0
    color: !pill ? "transparent" : tone === "online" ? Theme.onlineBg : tone === "warning" ? Theme.warningBg
        : tone === "danger" ? Theme.dangerBg : tone === "brand" ? Theme.tint : Theme.canvas
    border.width: pill && tone === "neutral" ? 1 : 0
    border.color: tone === "online" ? Theme.onlineBorder : tone === "warning" ? Theme.warningBorder
        : tone === "danger" ? Theme.dangerBorder : tone === "brand" ? Theme.tintBorder : Theme.line
    Rectangle {
        x: badge.inset; width: 6; height: 6; radius: 3
        anchors.verticalCenter: parent.verticalCenter
        color: badge.dotColor
    }
    PlainLabel {
        id: label
        anchors.left: parent.left; anchors.leftMargin: badge.inset + 12
        anchors.right: parent.right; anchors.rightMargin: badge.inset
        anchors.verticalCenter: parent.verticalCenter
        font.pixelSize: Theme.caption
        font.weight: badge.pill ? Font.Medium : Font.Normal
        color: badge.tone === "danger" ? Theme.danger : badge.tone === "warning" ? Theme.warningText
            : badge.selected ? Theme.selectedSecondary : !badge.pill ? Theme.secondary
            : badge.tone === "online" ? Theme.onlineText : badge.tone === "brand" ? Theme.accentText : Theme.secondary
    }
}
