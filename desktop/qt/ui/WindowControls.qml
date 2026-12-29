pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import "../components" as Views

Row {
    id: controls
    required property Window targetWindow
    required property real buttonWidth
    required property real buttonHeight
    signal closeRequested()
    // Win32 consumes the maximize bounds in logical window coordinates.
    readonly property rect maximizeButtonRect: Qt.rect(x + maximize.x, y + maximize.y, maximize.width, maximize.height)

    component WindowButton: AbstractButton {
        id: action
        required property string glyph
        implicitWidth: controls.buttonWidth
        implicitHeight: controls.buttonHeight
        hoverEnabled: true
        readonly property bool held: down || (action === maximize && controls.targetWindow.maximizePressed)
        readonly property bool hot: hovered || held || visualFocus || (action === maximize && controls.targetWindow.maximizeHovered)
        background: Rectangle {
            color: !action.hot ? "transparent"
                : action.glyph === "close" ? (action.held ? Views.Theme.dangerPressed : Views.Theme.dangerSolid)
                : action.held ? Views.Theme.pressedSurface : Views.Theme.rowSelected
            border.color: action.visualFocus ? Views.Theme.accent : "transparent"
        }
        contentItem: Item {
            UtilityIcon {
                anchors.centerIn: parent
                glyph: action.glyph
                ink: action.hot && glyph === "close" ? Views.Theme.primaryText : Views.Theme.ink
            }
        }
    }
    WindowButton {
        objectName: "minimizeButton"; text: qsTr("最小化"); glyph: "minimize"
        onClicked: controls.targetWindow.showMinimized()
    }
    WindowButton {
        id: maximize
        objectName: "maximizeButton"
        glyph: controls.targetWindow.visibility === Window.Maximized ? "restore" : "maximize"
        text: controls.targetWindow.visibility === Window.Maximized ? qsTr("还原") : qsTr("最大化")
        onClicked: controls.targetWindow.toggleMaximized()
    }
    WindowButton {
        objectName: "closeButton"; text: qsTr("关闭"); glyph: "close"
        onClicked: controls.closeRequested()
    }
}
