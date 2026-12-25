import QtQuick
import QtQuick.Controls.Basic

ProgressBar {
    id: control
    padding: 0
    implicitHeight: 4
    background: Rectangle { radius: height / 2; color: Theme.lineStrong }
    contentItem: Item {
        Rectangle {
            radius: height / 2; color: control.enabled ? Theme.primary : Theme.muted
            height: parent.height; width: parent.width * control.position
            x: control.mirrored ? parent.width - width : 0
        }
    }
}
