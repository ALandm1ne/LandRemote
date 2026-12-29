pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Layouts

// Local controls, available in both control and read-only sessions.
ColumnLayout {
    id: controls
    required property QtObject viewport
    // The shared control center can also be used without a live presentation.
    property var viewportInfo: null
    property var settings: null
    readonly property bool devicePrefs: !!settings?.supported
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
                textRole: "numeric"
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
        textRole: "numeric"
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
        textRole: "numeric"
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
        visible: controls.devicePrefs || (!!controls.viewport?.pannable && controls.viewport.scaleMode !== "fit")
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
            visible: !!controls.viewport?.pannable && controls.viewport.scaleMode !== "fit"
            variant: "quiet"
            implicitHeight: 30
            horizontalPadding: 8
            text: qsTr("居中视野")
            Accessible.description: qsTr("Ctrl+Alt+方向键平移，Ctrl+Alt+Home 居中")
            onClicked: controls.viewport.resetPan()
        }
    }
    KleinSwitch {
        objectName: "viewerDefaultWindowed"
        Layout.fillWidth: true
        Layout.preferredHeight: 38
        visible: controls.devicePrefs
        trailingIndicator: true
        text: qsTr("下次以窗口模式打开")
        checked: controls.settings?.defaultWindowed ?? true
        onClicked: controls.viewport.setDefaultWindowed(checked)
    }
    KleinSwitch {
        objectName: "viewerRememberBounds"
        Layout.fillWidth: true
        Layout.preferredHeight: 38
        visible: controls.devicePrefs
        trailingIndicator: true
        text: qsTr("记住窗口位置和大小")
        checked: controls.settings?.rememberWindowBounds ?? true
        onClicked: controls.viewport.setRememberWindowBounds(checked)
    }
    RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: 38
        visible: controls.devicePrefs
        PlainLabel {
            Layout.fillWidth: true
            font.pixelSize: Theme.caption
            color: Theme.secondary
            text: controls.settings?.overridden ? qsTr("已为本设备设置") : qsTr("跟随全局设置")
        }
        ViewButton {
            objectName: "viewerInheritViewport"
            variant: "quiet"
            implicitHeight: 30
            horizontalPadding: 8
            text: qsTr("恢复全局设置")
            enabled: !!controls.settings?.overridden
            onClicked: controls.viewport.resetViewportOverrides()
        }
    }
    PlainLabel {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        visible: controls.devicePrefs && text.length > 0
        color: Theme.warningText
        font.pixelSize: Theme.caption
        wrapMode: Text.Wrap
        text: controls.settings?.error || ""
    }
}
