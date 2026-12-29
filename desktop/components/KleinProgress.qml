import QtQuick
import QtQuick.Controls.Basic

ProgressBar {
    id: control
    padding: 0
    implicitHeight: 4
    background: Rectangle { radius: height / 2; color: Theme.lineStrong }
    contentItem: Item {
        id: track
        clip: true
        property real phase: 0
        NumberAnimation on phase {
            from: 0; to: 1; duration: 1150
            loops: Animation.Infinite
            running: control.indeterminate && control.visible && control.enabled
        }
        Rectangle {
            radius: height / 2; color: control.enabled ? Theme.primary : Theme.muted
            height: track.height
            width: track.width * (control.indeterminate ? 0.32 : control.position)
            readonly property real offset: control.indeterminate ? (track.width + width) * track.phase - width : 0
            x: control.mirrored ? track.width - width - offset : offset
        }
    }
}
