pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Layouts
import "../qt/ui" as Icons
// The workbench manages inbound sharing independently of any outbound viewer.
Rectangle {
    id: banner
    required property string status
    property string controllerName: ""
    required property bool canRevoke
    required property bool busy
    property bool sharing: true
    property Component details
    readonly property bool compact: width < 460
    readonly property bool spanDetails: !sharing || width < 700
    signal revokeRequested()
    signal disconnectRequested()
    implicitHeight: grid.implicitHeight + (sharing ? 14 : 0)
    color: sharing ? Theme.warningBg : Theme.sidebar
    Rectangle { width: parent.width; height: 1; color: banner.sharing ? Theme.warningBorder : Theme.line }
    GridLayout {
        id: grid
        anchors.verticalCenter: parent.verticalCenter
        x: Theme.spaceLG
        width: parent.width - 2 * x
        columns: 2
        columnSpacing: 10; rowSpacing: 4
        RowLayout {
            visible: banner.sharing
            Layout.row: 0; Layout.column: 0
            Layout.columnSpan: banner.compact ? 2 : 1
            Layout.fillWidth: true; Layout.minimumWidth: 0
            spacing: 7
            Icons.UtilityIcon { glyph: "shield"; ink: Theme.warning; implicitWidth: 18; implicitHeight: 18 }
            PlainLabel {
                objectName: "inboundStatus"
                Layout.minimumWidth: 0
                text: !banner.controllerName ? banner.status
                    : banner.canRevoke ? qsTr("正在被 %1 控制").arg(banner.controllerName)
                    : qsTr("%1 正在观看本机屏幕").arg(banner.controllerName)
                color: Theme.warningText
                font.pixelSize: Theme.compact; font.weight: Font.DemiBold
            }
            PlainLabel {
                visible: banner.canRevoke
                text: qsTr("·  允许键鼠"); color: Theme.warningText; font.pixelSize: Theme.compact
            }
            Item { Layout.fillWidth: true }
        }
        RowLayout {
            visible: banner.sharing
            Layout.row: banner.compact ? 1 : 0
            Layout.column: banner.compact ? 0 : 1
            Layout.columnSpan: banner.compact ? 2 : 1
            Layout.rowSpan: !banner.spanDetails && banner.details ? 2 : 1
            Layout.alignment: Qt.AlignRight
            spacing: 8
            ViewButton {
                objectName: "revokeInbound"
                visible: banner.canRevoke
                enabled: banner.canRevoke && !banner.busy
                text: qsTr("切换为仅观看")
                Accessible.description: qsTr("保留屏幕共享，切换为仅观看")
                onClicked: banner.revokeRequested()
            }
            ViewButton {
                objectName: "endInbound"
                enabled: !banner.busy; role: "destructive"
                text: qsTr("停止共享")
                onClicked: banner.disconnectRequested()
            }
        }
        Loader {
            visible: !!item
            Layout.row: !banner.sharing ? 0 : banner.compact ? 2 : 1
            Layout.column: 0
            Layout.columnSpan: banner.spanDetails ? 2 : 1
            Layout.fillWidth: true; Layout.minimumWidth: 0
            Layout.preferredHeight: banner.sharing ? 24 : 30
            sourceComponent: banner.details
        }
    }
}
