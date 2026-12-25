pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Layouts

// Local controls, available in both control and read-only sessions.
ColumnLayout {
    id: controls
    required property QtObject viewport
    spacing: 0

    RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: 40
        spacing: 8
        ColumnLayout {
            spacing: 0
            PlainLabel { text: qsTr("画面缩放") }
            PlainLabel {
                objectName: "manualZoomLabel"
                visible: !!controls.viewport?.manualZoom
                color: Theme.secondary
                font.pixelSize: Theme.caption
                text: visible ? qsTr("手动 %1%").arg(Math.round(controls.viewport.effectiveScale * 100)) : ""
            }
        }
        Item { Layout.fillWidth: true }
        KleinSegmented {
            Layout.preferredWidth: 216
            currentValue: controls.viewport?.manualZoom ? "" : controls.viewport?.scaleMode
            model: [
                {objectName: "viewportFitButton", label: qsTr("适应"), value: "fit"},
                {objectName: "viewportModeButton", label: qsTr("1:1 原画"), value: "actual_1to1"},
                {objectName: "viewportFillButton", label: qsTr("填充"), value: "fill"}
            ]
            onChosen: mode => controls.viewport.scaleMode = mode
        }
    }
    RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: 38
        spacing: 12
        visible: !!controls.viewport?.pannable && controls.viewport.scaleMode !== "fit"
        KleinSwitch {
            objectName: "edgePanSwitch"
            Layout.fillWidth: true
            trailingIndicator: true
            text: qsTr("边缘跟随平移")
            checked: !!controls.viewport?.edgePanEnabled
            onToggled: controls.viewport.edgePanEnabled = checked
        }
        ViewButton {
            objectName: "resetPanButton"
            variant: "quiet"
            implicitHeight: 30
            horizontalPadding: 8
            text: qsTr("居中视野")
            onClicked: controls.viewport.resetPan()
        }
    }
}
