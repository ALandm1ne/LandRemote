import QtQuick
import QtQuick.Controls.Basic

// Peer names, release notes and host messages must never load rich content.
Label {
    textFormat: Text.PlainText
    elide: Text.ElideRight
    color: Theme.ink
    font.family: Theme.fontFamily
    font.pixelSize: Theme.body
    font.features: ({ "tnum": 1 })
}
