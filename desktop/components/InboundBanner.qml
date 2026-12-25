pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Layouts
import "../qt/ui" as Icons
// The workbench manages inbound sharing independently of any outbound viewer.
Rectangle {
    id: banner
    required property string status
    required property bool canRevoke
    required property bool busy
    readonly property bool compact: width < 460
    signal revokeRequested()
    signal disconnectRequested()
    implicitHeight: compact ? 72 : 46
    color: Theme.warningBg
    Rectangle { width: parent.width; height: 1; color: Theme.warningBorder }
    GridLayout {
        anchors.fill: parent
        anchors.leftMargin: 16; anchors.rightMargin: 16
        anchors.topMargin: 7; anchors.bottomMargin: 7
        columns: banner.compact ? 1 : 2
        columnSpacing: 10; rowSpacing: 4
        RowLayout {
            Layout.fillWidth: true; Layout.minimumWidth: 0
            spacing: 7
            Icons.UtilityIcon { glyph: "shield"; ink: Theme.warning; implicitWidth: 18; implicitHeight: 18 }
            PlainLabel {
                objectName: "inboundStatus"
                Layout.minimumWidth: 0
                text: banner.status; color: Theme.warningText
                font.pixelSize: Theme.compact; font.weight: Font.DemiBold
            }
            PlainLabel {
                visible: banner.canRevoke
                text: qsTr("·  允许键鼠"); color: Theme.warningText; font.pixelSize: Theme.compact
            }
            Item { Layout.fillWidth: true }
        }
        RowLayout {
            Layout.alignment: Qt.AlignRight
            spacing: 8
            ViewButton {
                objectName: "revokeInbound"
                enabled: banner.canRevoke && !banner.busy
                text: qsTr("撤销键鼠")
                Accessible.description: qsTr("保留屏幕共享，切换为仅观看")
                onClicked: banner.revokeRequested()
            }
            ViewButton {
                objectName: "endInbound"
                enabled: !banner.busy; variant: "danger"
                text: qsTr("断开入站")
                onClicked: banner.disconnectRequested()
            }
        }
    }
}
