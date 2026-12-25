import QtQuick
import "../components" as Views

// An isolated viewer input sink. Its only output is a pair of local counters.
FocusScope {
    id: root
    property int presses: 0
    property int releases: 0
    Item {
        id: sink
        objectName: "inputSink"
        anchors.fill: parent
        focus: true
        Keys.onPressed: event => { root.presses++; event.accepted = true }
        Keys.onReleased: event => { root.releases++; event.accepted = true }
    }
    Views.SessionControlCenter {
        objectName: "center"
        sessionId: "composition-fixture"
        deviceName: "合成视频测试"
        returnFocusTo: sink
    }
}
