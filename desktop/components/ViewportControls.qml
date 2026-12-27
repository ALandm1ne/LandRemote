pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Layouts

// Local controls, available in both control and read-only sessions.
ColumnLayout {
    id: controls
    required property QtObject viewport
    // The shared control center can also be used without a live presentation.
    property var viewportInfo: null
    spacing: 0

    function dimensions(width, height) {
        return width > 0 && height > 0 ? width + "×" + height : "—"
    }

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
                {objectName: "viewportModeButton", label: qsTr("1:1"), value: "actual_1to1"},
                {objectName: "viewportFillButton", label: qsTr("填充"), value: "fill"}
            ]
            onChosen: mode => controls.viewport.scaleMode = mode
        }
    }
    PlainLabel {
        objectName: "viewportBadge"
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        Layout.bottomMargin: 3
        visible: !!controls.viewportInfo && controls.viewport?.scaleMode === "actual_1to1"
            && !controls.viewport.manualZoom
        wrapMode: Text.Wrap
        color: controls.viewportInfo?.pixelExact ? Theme.accentText : Theme.secondary
        font.pixelSize: Theme.caption
        text: {
            const info = controls.viewportInfo
            if (!info || !visible) return ""
            if (!info.pixelExact) {
                const reason = info.reason || qsTr("无法验证最终采样")
                return info.encodedWidth > 0
                    ? qsTr("当前缩放 %1% · %2").arg(Math.round(controls.viewport.effectiveScale * 100)).arg(reason)
                    : reason
            }
            if (info.sourcePixelExact) return qsTr("1:1 原画")
            return info.scaled ? qsTr("1:1 视频像素 · 已缩编") : qsTr("1:1 视频像素")
        }
    }
    PlainLabel {
        objectName: "viewportDimensions"
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        Layout.bottomMargin: 4
        visible: !!controls.viewportInfo
        wrapMode: Text.Wrap
        color: Theme.secondary
        font.pixelSize: Theme.caption
        text: {
            const info = controls.viewportInfo
            if (!info) return ""
            return qsTr("显示 %1 · 编码 %2 · 画布 %3")
                .arg(controls.dimensions(info.sourceWidth, info.sourceHeight))
                .arg(controls.dimensions(info.encodedWidth, info.encodedHeight))
                .arg(controls.dimensions(info.canvasWidth, info.canvasHeight))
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
            Accessible.description: qsTr("Ctrl+Alt+方向键平移，Ctrl+Alt+Home 居中")
            onClicked: controls.viewport.resetPan()
        }
    }
}
