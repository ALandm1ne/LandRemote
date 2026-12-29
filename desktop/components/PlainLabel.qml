import QtQuick
import QtQuick.Controls.Basic

// Peer names, release notes and host messages must never load rich content.
Label {
    property string textRole: "body"
    textFormat: Text.PlainText
    elide: Text.ElideRight
    color: Theme.ink
    font.family: textRole === "mono" ? Theme.monoFontFamily : Theme.fontFamily
    font.pixelSize: textRole === "caption" ? Theme.caption : Theme.body
    font.features: textRole === "numeric" ? ({ "tnum": 1 }) : ({})
}
