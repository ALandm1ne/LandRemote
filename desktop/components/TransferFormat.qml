pragma Singleton
import QtQuick

QtObject {
    readonly property var units: ["B", "KB", "MB", "GB", "TB", "PB"]
    function size(bytes) {
        if (bytes == null || !Number.isFinite(bytes) || bytes < 0) return "—"
        let index = 0
        while (bytes >= 1024 && index < units.length - 1) {
            bytes /= 1024
            ++index
        }
        return bytes.toFixed(index ? 1 : 0) + " " + units[index]
    }
    function speed(bytesPerSecond) {
        const amount = size(bytesPerSecond)
        return amount === "—" ? amount : amount + "/s"
    }
}
