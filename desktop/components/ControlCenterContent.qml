pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts

// The native viewer and the portable session overlay own input and dispatch.
// Both present the same scaling, capability-gated actions and pinned exit.
ColumnLayout {
    id: home
    property string title: qsTr("控制中心")
    property string deviceName: ""
    property alias headerActions: header.data
    property alias navigation: links.data
    property QtObject viewport: null
    required property var actions
    required property bool actionsAvailable
    property var viewerShortcuts: ({})
    property var remoteHostUpdate: null
    property bool canRequestHostUpdate: false
    property bool fileManagerAvailable: false
    property string fileManagerName: "sessionFileManager"
    signal actionRequested(string actionId)
    signal fileManagerRequested()
    spacing: Theme.spaceSM

    function destructive(action) {
        return action.destructive === true || action.id === "disconnect" || action.id === "lock"
    }
    component SessionAction: ViewButton {
        required property var modelData
        objectName: modelData.buttonName || "sessionAction." + modelData.id
        readonly property string chord: home.viewerShortcuts[modelData.id] || ""
        readonly property string hint: chord === "disabled" ? "" : chord
        Accessible.description: hint
        ToolTip.visible: hovered && hint.length > 0
        ToolTip.delay: 300
        ToolTip.text: hint
        Layout.fillWidth: true
        text: modelData.label || qsTr("未命名操作")
        enabled: home.actionsAvailable && !!modelData.id && !!modelData.label && modelData.enabled === true
        variant: home.destructive(modelData) ? "danger" : "secondary"
        onClicked: home.actionRequested(modelData.id)
    }
    // Instantiator keeps action objects in the viewer's QObject tree, so
    // native callers can resolve the same hooks as accessibility and QML.
    component ActionList: Instantiator {
        id: list
        required property Item container
        delegate: SessionAction { parent: list.container }
        onObjectRemoved: (index, object) => {
            if (!object) return
            object.objectName = ""
            object.parent = null
        }
    }

    ScrollView {
        id: scroll
        objectName: "sessionScroll"
        readonly property bool needsScroll: controls.implicitHeight > availableHeight + 1
        Layout.fillWidth: true; Layout.fillHeight: true
        Layout.minimumHeight: 0
        Layout.preferredHeight: controls.implicitHeight
        implicitHeight: controls.implicitHeight
        clip: true
        contentWidth: availableWidth
        contentHeight: controls.implicitHeight
        ScrollBar.vertical.policy: needsScroll ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
        ColumnLayout {
            id: controls
            width: scroll.availableWidth - (scroll.needsScroll ? Math.max(12, scroll.ScrollBar.vertical.width + 6) : 0)
            spacing: Theme.spaceSM
            RowLayout {
                id: header
                Layout.fillWidth: true
                Layout.topMargin: Theme.spaceXS
                spacing: Theme.spaceSM
                PlainLabel {
                    objectName: "controlCenterHeading"
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    text: home.title
                    font.pixelSize: Theme.title; font.weight: Font.DemiBold
                }
            }
            PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                text: home.deviceName; visible: !!text
                color: Theme.secondary; font.pixelSize: Theme.compact
            }
            RowLayout {
                objectName: "remoteHostUpdateNotice"
                visible: home.remoteHostUpdate?.eligible === true
                Layout.fillWidth: true
                spacing: Theme.spaceSM
                PlainLabel {
                    Layout.fillWidth: true
                    text: qsTr("宿主有可用官方更新")
                    textRole: "caption"
                    color: Theme.secondary
                    wrapMode: Text.Wrap
                }
                ViewButton {
                    objectName: "remoteHostUpdateButton"
                    enabled: home.actionsAvailable && home.canRequestHostUpdate
                    text: qsTr("远程更新宿主")
                    role: "quiet"
                    implicitHeight: Theme.compactControlHeight
                    onClicked: home.actionRequested("remoteHostUpdate")
                }
            }
            KleinGroup {
                visible: !!home.viewport
                variant: "plain"
                padding: Theme.spaceMD
                RowLayout {
                    Layout.fillWidth: true
                    Layout.preferredHeight: Theme.rowHeight
                    spacing: Theme.spaceSM
                    ColumnLayout {
                        spacing: 0
                        PlainLabel { text: qsTr("画面缩放") }
                        PlainLabel {
                            textRole: "numeric"
                            objectName: "manualZoomLabel"
                            visible: !!home.viewport?.manualZoom
                            color: Theme.secondary
                            font.pixelSize: Theme.caption
                            text: visible ? qsTr("手动 %1%").arg(Math.round(home.viewport.effectiveScale * 100)) : ""
                        }
                    }
                    Item { Layout.fillWidth: true }
                    KleinSegmented {
                        Accessible.name: qsTr("画面缩放")
                        Layout.preferredWidth: 216
                        currentValue: home.viewport?.manualZoom ? "" : home.viewport?.scaleMode
                        model: [
                            {objectName: "viewportFitButton", label: qsTr("适应"), value: "fit"},
                            {objectName: "viewportModeButton", label: qsTr("1:1"), value: "actual_1to1"},
                            {objectName: "viewportFillButton", label: qsTr("填充"), value: "fill"}
                        ]
                        onChosen: mode => home.viewport.scaleMode = mode
                    }
                }
            }
            ColumnLayout {
                id: links
                Layout.fillWidth: true
                visible: children.length > 0
                spacing: Theme.spaceSM
            }
            PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap
                visible: !home.viewport && !home.fileManagerAvailable && !home.actions?.length
                    && home.remoteHostUpdate?.eligible !== true
                color: Theme.secondary
                text: qsTr("当前会话没有提供操作。")
            }
            ViewButton {
                objectName: home.fileManagerName
                visible: home.fileManagerAvailable && home.actionsAvailable
                Layout.fillWidth: true
                text: qsTr("文件管理")
                onClicked: home.fileManagerRequested()
            }
            ActionList {
                container: controls
                model: (home.actions || []).filter(action => action.id !== "disconnect")
                    .sort((a, b) => Number(home.destructive(a)) - Number(home.destructive(b)))
            }
        }
    }
    Rectangle {
        objectName: "sessionActionDivider"
        visible: exits.count > 0
        Layout.fillWidth: true
        implicitHeight: 1
        color: Theme.line
    }
    ActionList {
        id: exits
        container: home
        model: (home.actions || []).filter(action => action.id === "disconnect")
    }
}
