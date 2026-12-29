import QtQuick
import QtQuick.Controls.Basic

// Device names, paths and failure messages can contain markup-like text.
ToolTip {
    id: tip
    delay: 500
    padding: Theme.spaceSM
    width: Math.min(implicitWidth, 420, Math.max(80, (parent?.Window.window?.width ?? 444) - 24))
    contentItem: PlainLabel {
        text: tip.text
        wrapMode: Text.Wrap
        elide: Text.ElideNone
        font.pixelSize: Theme.compact
        color: Theme.glassText
    }
    background: Rectangle { radius: Theme.radius; color: Theme.midnight; border.color: Theme.glassBorder }
}
