import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts

Control {
    id: footer
    default property alias actions: buttons.data
    property Component leading
    property bool balanced: false
    padding: Theme.dialogPadding
    topPadding: 0
    Layout.fillWidth: true
    contentItem: RowLayout {
        spacing: Theme.dialogActionSpacing
        Loader {
            sourceComponent: footer.leading
            visible: !!item
        }
        Item { visible: !footer.balanced; Layout.fillWidth: true; Layout.preferredWidth: 0 }
        RowLayout {
            id: buttons
            // The cluster owns sizing. In balanced mode each cell expands equally.
            onChildrenChanged: {
                for (const button of children) {
                    button.Layout.fillWidth = true
                    button.Layout.minimumWidth = 72
                    button.Layout.preferredHeight = Theme.controlHeight
                }
            }
            Layout.fillWidth: footer.balanced
            Layout.minimumHeight: Theme.controlHeight
            uniformCellSizes: footer.balanced
            spacing: Theme.dialogActionSpacing
        }
    }
}
